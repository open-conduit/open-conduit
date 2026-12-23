package runtime

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// An attempt can finish its Work while input for that Work is accepted but
// not yet routed. Some of that input can't be routed until the attempt ends
// (it is for another binding), and some is waiting out a route failure's
// backoff, so the result never waits for it: the attempt is recorded, its
// Work stays ready, and a settlement records that the Work's completion is
// waiting for the input. Input that queues starts the next attempt, which
// drops the settlement. When none of it turns out to be input (no route
// took it, routing gave up on it, an operator skipped it), the settlement
// pass (Scheduler.SettleCompleted) completes the Work.

const settlementNamespace = "core.scheduler.settlements"

// settlement is Work an attempt completed ahead of its unrouted input.
type settlement struct{ WorkID, ExecutionID domain.ID }

// completedWorkInTx is the state Work w takes when its attempt x ends
// completed: ready while it has input to read or unrouted input that may
// become some (recording the settlement), else completed.
func completedWorkInTx(tx storage.Tx, w domain.Work, x domain.ID) (domain.WorkState, error) {
	pending, err := pendingInputs(tx, w.ID)
	if err != nil {
		return "", err
	}
	if len(pending) > 0 {
		return domain.WorkReady, nil
	}
	unrouted, err := unroutedInputTo(tx, w, 0, 0)
	if err != nil {
		return "", err
	}
	if len(unrouted) == 0 {
		return domain.WorkCompleted, nil
	}
	return domain.WorkReady, putJSON(tx, settlementNamespace, identity(string(w.ID)), settlement{WorkID: w.ID, ExecutionID: x})
}

// settledInTx judges one settlement. due is false while its Work still has
// unrouted input. A due one is over: complete says whether its Work w is to
// be completed, or has moved on (it has input queued, another attempt, or
// has ended).
func settledInTx(tx storage.Tx, s settlement) (w domain.Work, due, complete bool, err error) {
	w, err = tx.Work(s.WorkID)
	if errors.Is(err, storage.ErrNotFound) {
		return w, true, false, nil
	}
	if err != nil {
		return w, false, false, err
	}
	if w.State != domain.WorkReady {
		return w, true, false, nil
	}
	xs, err := tx.ListExecutions(w.ID)
	if err != nil {
		return w, false, false, err
	}
	var latest domain.Execution
	for _, x := range xs {
		if x.Attempt > latest.Attempt {
			latest = x
		}
	}
	if latest.ID != s.ExecutionID {
		return w, true, false, nil
	}
	pending, err := pendingInputs(tx, w.ID)
	if err != nil {
		return w, false, false, err
	}
	if len(pending) > 0 {
		return w, true, false, nil
	}
	unrouted, err := unroutedInputTo(tx, w, 0, 0)
	return w, err == nil && len(unrouted) == 0, true, err
}

// SettleCompleted is the settlement pass: it completes Work whose attempt
// completed it ahead of unrouted input, once all of that input is routed and
// none of it was for the Work to read. The daemon runs it after routing. It
// looks in a read-only view and writes only for a settlement that is due,
// judging it again in the write.
func (s *Scheduler) SettleCompleted(ctx context.Context) error {
	var ready []settlement
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		ready = nil
		rows, err := tx.List(settlementNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var v settlement
			if err = json.Unmarshal(row.Value, &v); err != nil {
				return err
			}
			_, due, _, err := settledInTx(tx, v)
			if err != nil {
				return err
			}
			if due {
				ready = append(ready, v)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, v := range ready {
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			key := identity(string(v.WorkID))
			var current settlement
			if err := getJSON(tx, settlementNamespace, key, &current); errors.Is(err, storage.ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
			w, due, complete, err := settledInTx(tx, current)
			if err != nil || !due {
				return err
			}
			if err = tx.Delete(settlementNamespace, key); err != nil || !complete {
				return err
			}
			w.State = domain.WorkCompleted
			if err = tx.PutWork(w, w.Revision); err != nil {
				return err
			}
			return workEndedInTx(tx, s.now(), w)
		}); err != nil {
			return err
		}
	}
	return nil
}

// InputBeforeCompletion is the unrouted input of the Work a result is about
// to complete, in acceptance order. The host offers it to the router before
// it calls Complete, so input that can be routed now is routed under the
// policy it arrived under, that of a running attempt. It is a courtesy, not
// a condition: Complete records the result whatever is still unrouted. A
// result that doesn't complete Work has none.
func (s *Scheduler) InputBeforeCompletion(ctx context.Context, ref domain.LeaseRef, result extension.Result) (ids []domain.ID, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		ids = nil
		kind := result.Outcome.Kind
		declared, err := declarationInTx(tx, ref)
		if err != nil {
			return err
		}
		if declared != nil && declared.Wait != nil {
			return nil
		}
		if declared != nil && declared.Outcome != nil {
			kind = declared.Outcome.Kind
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		if kind != domain.OutcomeCompleted && !(kind == domain.OutcomeHandoff && s.options.WorkKinds[w.Kind].RunOnce) {
			return nil
		}
		events, err := unroutedInputTo(tx, w, 0, 0)
		for _, a := range events {
			ids = append(ids, a.Event.ID)
		}
		return err
	})
	return ids, err
}
