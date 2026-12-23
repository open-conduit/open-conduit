package runtime

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// continuationNamespace holds, by Work, the Timer whose Event the Work was to
// go on with and the causal limits refused for good: a retry coming due, or a
// handoff's continuation. Releasing the Work arms it again.
const continuationNamespace = "core.causal.continuations"

// holdRefusedInTx holds Work whose progress the causal limits refused, so it
// shows as stuck, with why and the way on, rather than as Work about to carry
// on. The root control Event records it in the Work's history. A hold already
// on the Work stands: releasing that one lets the Work go on too.
func holdRefusedInTx(tx storage.Tx, now time.Time, work domain.Work, event domain.Event, reason string) error {
	if _, held, err := HoldInTx(tx, work.ID); err != nil || held {
		return err
	}
	event.WorkID, event.OccurredAt, event.ReceivedAt = work.ID, now, now
	accepted, _, err := AcceptInTx(tx, work.ScopeID, event)
	if err != nil {
		return err
	}
	if err = tx.MarkRouted(accepted.Event.ID, "", "control"); err != nil {
		return err
	}
	return putJSON(tx, holdNamespace, identity(string(work.ID)), Hold{EventID: accepted.Event.ID, Reason: reason, At: now.UTC()})
}

// holdContinuationInTx holds the Work that timer's Event was to carry on, and
// keeps the timer for the release (rearmContinuationInTx).
func holdContinuationInTx(tx storage.Tx, now time.Time, timer domain.Timer, refusal error) error {
	work, err := tx.Work(timer.Event.WorkID)
	if err != nil {
		return err
	}
	if work.State.Terminal() {
		return nil
	}
	if err = putJSON(tx, continuationNamespace, identity(string(work.ID)), timer); err != nil {
		return err
	}
	what := "its next retry"
	if timer.Event.Type == handoffType {
		what = "its continuation after a handoff"
	}
	reason := refusalText(what, refusal) + "; release the hold to let it go on"
	data, _ := json.Marshal(struct {
		EventID domain.ID
		Type    string
		Reason  string
	}{timer.Event.ID, timer.Event.Type, reason})
	// The parent is the release a second refusal follows, so each has its own
	// record.
	key := identity(string(timer.Event.ID), string(timer.Event.CausationID))
	return holdRefusedInTx(tx, now, work, domain.Event{ID: domain.ID("continuation-blocked/" + key), Type: "core.continuation.blocked", Source: "core.causal", DeliveryID: "continuation-blocked/" + key, Data: domain.Payload{Schema: "core.continuation.blocked.v1", Data: data}}, "It can't go on: "+reason)
}

// resumeRefusedInTx lets Work go on past what the causal limits refused, once
// an operator released its hold (release is that control Event): the operator's
// decision is the outside input its next Event derives from.
func resumeRefusedInTx(tx storage.Tx, now time.Time, limits CausalLimits, work, release domain.ID) error {
	if err := rearmContinuationInTx(tx, now, work, release); err != nil {
		return err
	}
	return unblockWaitsInTx(tx, now, limits, work, release)
}

// rearmContinuationInTx arms the Work's refused continuation to fire now, as
// caused by release.
func rearmContinuationInTx(tx storage.Tx, now time.Time, id, release domain.ID) error {
	key := identity(string(id))
	var timer domain.Timer
	if err := getJSON(tx, continuationNamespace, key, &timer); errors.Is(err, storage.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := tx.Delete(continuationNamespace, key); err != nil {
		return err
	}
	work, err := tx.Work(id)
	if err != nil {
		return err
	}
	if timer.Event.Type == retryDueType {
		// A manual retry or a later failure has replaced this one.
		state, err := retryState(tx, id)
		if errors.Is(err, storage.ErrNotFound) || err == nil && state.RetryEventID != timer.Event.ID {
			return nil
		}
		if err != nil {
			return err
		}
	}
	timer.Revision, timer.FireAt, timer.Event.CausationID = 0, now, release
	return armDeclaredTimerInTx(tx, now, work.ScopeID, timer)
}
