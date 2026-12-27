package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Operator controls for an Event routing is stuck on or gave up on (issue
// #342). Each commits an accepted core.manual control event naming the
// Event, so the action shows in the Work's history beside it.

type eventControlPayload struct {
	Reason  string    `json:"reason"`
	EventID domain.ID `json:"event_id"`
	// RoutedAs is the copy a reroute accepted, when it made one.
	RoutedAs domain.ID `json:"routed_as,omitempty"`
}

// eventScopeInTx is the Scope an Event was accepted into, even when its
// identity no longer resolves (the Work it named is gone).
func eventScopeInTx(tx storage.Tx, a domain.AcceptedEvent) (domain.ID, error) {
	if scope, err := scopeForEvent(tx, a); err == nil && scope != "" {
		return scope, nil
	}
	var scope domain.ID
	err := getJSON(tx, acceptanceNamespace, identity(string(a.Event.ID)), &scope)
	if errors.Is(err, storage.ErrNotFound) || err == nil && scope == "" {
		return "", storage.ErrInvalid
	}
	return scope, err
}

// eventControlInTx accepts the control event recording an action on a.
func (c *Control) eventControlInTx(ctx context.Context, tx storage.Tx, a domain.AcceptedEvent, delivery, typ string, payload eventControlPayload) (domain.ID, domain.ID, error) {
	scope, err := eventScopeInTx(tx, a)
	if err != nil {
		return "", "", err
	}
	var work domain.ID
	if w, e := routeOwner(tx, a.Event); e == nil && w.ScopeID == scope {
		work = w.ID
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	accepted, _, err := c.acceptInTx(ctx, tx, scope, ManualEvent{WorkID: work, DeliveryID: delivery, Data: domain.Payload{Schema: typ + ".v1", Data: b}}, typ)
	if err != nil {
		return "", "", err
	}
	return accepted.Event.ID, work, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// priorEventControl is what old, an earlier control under the same key,
// recorded, or ErrConflict when it acted on another Event.
func priorEventControl(old domain.AcceptedEvent, event domain.ID) (eventControlPayload, error) {
	var p eventControlPayload
	if err := json.Unmarshal(old.Event.Data.Data, &p); err != nil {
		return p, err
	}
	if p.EventID != event {
		return p, storage.ErrConflict
	}
	return p, nil
}

// SkipEvent routes an unrouted Event as skipped, so the Work it holds can
// take its later input. The routes are not asked about it again.
func (c *Control) SkipEvent(ctx context.Context, event domain.ID, reason, key string) (control domain.ID, err error) {
	if !validDelivery(key) {
		return "", storage.ErrInvalid
	}
	delivery := "skip-event/" + key
	err = c.transact(ctx, func(tx storage.Tx) error {
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e == nil {
				_, e = priorEventControl(old, event)
			}
			if e != nil {
				return e
			}
			control = old.Event.ID
			return nil
		}
		a, e := tx.Event(event)
		if e != nil {
			return e
		}
		if a.Routed {
			return storage.ErrConflict
		}
		var work domain.ID
		if control, work, e = c.eventControlInTx(ctx, tx, a, delivery, "core.manual.skip_event", eventControlPayload{Reason: reason, EventID: event}); e != nil {
			return e
		}
		rec := RouteRecord{EventID: event, WorkID: work, Generation: c.router.options.Generation, Policy: DispositionSkipped, Reason: "operator", Error: reason}
		if f, ok, e := RouteFailureInTx(tx, event); e != nil {
			return e
		} else if ok {
			rec.Route, rec.Attempts = f.Route, f.Attempts
		}
		if e = putJSON(tx, routeNamespace, identity(string(event)), rec); e != nil {
			return e
		}
		if e = tx.Delete(routeFailureNamespace, routeFailureKey(event)); e != nil {
			return e
		}
		if a.Event.Type == retryDueType {
			if e = retrySkippedInTx(tx, c.now(), a.Event); e != nil {
				return e
			}
		}
		return tx.MarkRouted(event, work, DispositionSkipped)
	})
	return
}

// retrySkippedInTx records that the retry due was for won't come: its Work
// stays blocked with no time to be tried at, so nothing reads it as retrying,
// and the Work that asked for it is told that it failed.
func retrySkippedInTx(tx storage.Tx, now time.Time, due domain.Event) error {
	state, err := retryState(tx, due.WorkID)
	if errors.Is(err, storage.ErrNotFound) || err == nil && state.RetryEventID != due.ID {
		return nil
	}
	if err != nil {
		return err
	}
	state.EligibleAt = time.Time{}
	if err = putJSON(tx, retryNamespace, identity(string(due.WorkID)), state); err != nil {
		return err
	}
	return childFailedInTx(tx, now, state.FailedExecutionID)
}

// copyID is the ID of the copy of event accepted under key (acceptCopyInTx).
func copyID(event domain.ID, key string) domain.ID {
	return domain.ID("reroute/" + identity(string(event), key))
}

// acceptCopyInTx accepts routed Event a again, as a copy to be routed like any
// new input: the same envelope, with whether it revises an item, which its route
// may go by, under an ID made from key.
func acceptCopyInTx(tx storage.Tx, now time.Time, a domain.AcceptedEvent, key string) (domain.AcceptedEvent, error) {
	scope, err := eventScopeInTx(tx, a)
	if err != nil {
		return domain.AcceptedEvent{}, err
	}
	copied := a.Event
	copied.ID = copyID(a.Event.ID, key)
	copied.DeliveryID = string(copied.ID)
	copied.ReceivedAt = now
	accepted, _, err := acceptInTx(tx, scope, copied)
	return accepted, err
}

// rerouteEventType records an operator's reroute (RerouteEvent).
const rerouteEventType = "core.manual.reroute_event"

// RerouteEvent routes an Event again. One still unrouted has its failures
// forgotten, so the next routing pass tries it at once; one routing gave up
// on or that was skipped is accepted again as a copy (the same envelope
// under a new ID), which is then routed like any new input. routed is the
// Event that will be routed. One whose words were erased has nothing left to
// route, so it is refused.
func (c *Control) RerouteEvent(ctx context.Context, event domain.ID, reason, key string) (control, routed domain.ID, err error) {
	if !validDelivery(key) {
		return "", "", storage.ErrInvalid
	}
	delivery := "reroute-event/" + key
	err = c.transact(ctx, func(tx storage.Tx) error {
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e != nil {
				return e
			}
			p, e := priorEventControl(old, event)
			if e != nil {
				return e
			}
			control, routed = old.Event.ID, p.RoutedAs
			if routed == "" {
				routed = p.EventID
			}
			return nil
		}
		a, e := tx.Event(event)
		if e != nil {
			return e
		}
		routed = event
		switch {
		case !a.Routed:
			if e = tx.Delete(routeFailureNamespace, routeFailureKey(event)); e != nil {
				return e
			}
		case a.Erased == nil && (a.Disposition == DispositionFailed || a.Disposition == DispositionSkipped):
			accepted, e := acceptCopyInTx(tx, c.now(), a, key)
			if e != nil {
				return e
			}
			routed = accepted.Event.ID
		default:
			return storage.ErrConflict
		}
		payload := eventControlPayload{Reason: reason, EventID: event}
		if routed != event {
			payload.RoutedAs = routed
		}
		control, _, e = c.eventControlInTx(ctx, tx, a, delivery, rerouteEventType, payload)
		return e
	})
	return
}
