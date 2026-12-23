package runtime

import (
	"context"
	"errors"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ActionEvent is the Event an authorised extension action produces
// (extension.ActionPlan). Only the action path accepts Events under
// extension.ActionSource; Type, key and data are the provider's, while the
// delivery identity (provider, action and the caller's request key), the
// source and the causal root are assigned here.
type ActionEvent struct {
	ScopeID, WorkID domain.ID
	// Target is the Work the action was invoked on, "" for the scope. It
	// differs from WorkID when the Event is addressed by a key instead.
	Target           domain.ID
	Provider, Action string
	Key              string
	Event            domain.Event
	// Actor is who invoked the action, as kind:id (the caller), and Via
	// the client it came through when that client acted for it.
	Actor, Via string
}

// actionTargetNamespace holds the Work each action was invoked on, by its
// Event: an Event addressed by a correlation key doesn't name it, and the
// request key must be a retry on that Work and a conflict on any other.
const actionTargetNamespace = "core.action.target"

// sameActionTarget is nil when old, an earlier action under the same key,
// was invoked on work ("" for the scope itself), else ErrConflict. An action
// from before targets were recorded is compared by its Event's Work, when it
// names one.
func sameActionTarget(tx storage.Tx, old domain.AcceptedEvent, work domain.ID) error {
	var target domain.ID
	err := getJSON(tx, actionTargetNamespace, identity(string(old.Event.ID)), &target)
	if errors.Is(err, storage.ErrNotFound) {
		if old.Event.WorkID == "" {
			return nil
		}
		target, err = old.Event.WorkID, nil
	}
	if err != nil {
		return err
	}
	if target != work {
		return storage.ErrConflict
	}
	return nil
}

// SubmitAction accepts an action's Event as an operator root of its own
// chain; a replay of the same request key returns the original.
func (c *Control) SubmitAction(ctx context.Context, a ActionEvent) (accepted domain.AcceptedEvent, added bool, err error) {
	delivery := a.Provider + "/" + a.Action + "/" + a.Key
	if a.ScopeID == "" || a.Provider == "" || a.Action == "" || !validManualType(a.Event.Type) || !validDelivery(a.Key) || !validDelivery(delivery) {
		return accepted, false, storage.ErrInvalid
	}
	var refusal error
	err = c.transact(ctx, func(tx storage.Tx) error {
		accepted, added, refusal = domain.AcceptedEvent{}, false, nil
		if old, dup, e := deliveryDuplicate(tx, domain.Event{Source: extension.ActionSource, DeliveryID: delivery}); e != nil || dup {
			accepted = old
			if e == nil {
				if s, er := scopeForEvent(tx, old); er != nil || s != a.ScopeID || old.Event.Type != a.Event.Type {
					return storage.ErrConflict
				}
				return sameActionTarget(tx, old, a.Target)
			}
			return e
		}
		if _, e := tx.Scope(a.ScopeID); e != nil {
			return e
		}
		if a.WorkID != "" {
			w, e := tx.Work(a.WorkID)
			if e != nil {
				return e
			}
			if w.ScopeID != a.ScopeID {
				return storage.ErrNotFound
			}
		}
		now := c.now()
		e := domain.Event{ID: domain.ID("action/" + identity(delivery)), Type: a.Event.Type, Source: extension.ActionSource, DeliveryID: delivery, OccurredAt: now, ReceivedAt: now, CorrelationKey: a.Event.CorrelationKey, WorkID: a.WorkID, Data: a.Event.Data, Actor: a.Actor, Via: a.Via, TraceParent: TraceParentFrom(ctx)}
		var err error
		accepted, added, err = AcceptInTx(tx, a.ScopeID, e)
		if errors.Is(err, ErrCausalRejected) {
			refusal = err
			return nil
		}
		if err != nil {
			return err
		}
		if err = putJSON(tx, actionTargetNamespace, identity(string(accepted.Event.ID)), a.Target); err != nil {
			return err
		}
		return auditAccepted(tx, a.ScopeID, accepted, added)
	})
	if err == nil && refusal != nil {
		return domain.AcceptedEvent{}, false, refusal
	}
	if err == nil && added {
		c.routeBestEffort(ctx, accepted.Event.ID)
		_ = c.transact(ctx, func(tx storage.Tx) error {
			a, e := tx.Event(accepted.Event.ID)
			if e == nil {
				accepted = a
			}
			return e
		})
	}
	return
}

// Act authorises call with its provider and accepts the Event it plans,
// under key (a replay of the same key returns the first Event). It is the
// one action path: the management API invokes it as the local operator,
// and an extension acting for a person on its own surface (Host.Act) with
// that person as caller. A refusal is the provider's *OperationError and
// leaves no Event. The message is the provider's, trimmed to 500 bytes.
func (c *Control) Act(ctx context.Context, name string, p extension.ActionProvider, call extension.ActionCall, key string) (accepted domain.AcceptedEvent, added bool, message string, err error) {
	// A replay returns the first Event without asking the provider again:
	// what it would decide now (a question already answered) is not what
	// it decided then.
	var target domain.ID
	if call.Target.Work != nil {
		target = call.Target.Work.ID
	}
	if old, ok, err := c.PriorAction(ctx, call.Target.Scope.ID, target, name, call.Action, key); err != nil || ok {
		return old, false, "", err
	}
	if err := refuseInput(ctx, p, call); err != nil {
		return accepted, false, "", err
	}
	plan, err := p.Invoke(ctx, call)
	if err != nil {
		return accepted, false, "", err
	}
	a := ActionEvent{ScopeID: call.Target.Scope.ID, Target: target, Provider: name, Action: call.Action, Key: key, Event: plan.Event, Actor: call.Caller.String(), Via: ViaFrom(ctx)}
	// An Event that names a correlation key is addressed by it (an answer
	// on a key no Work owns, say); one without is the target Work's.
	if call.Target.Work != nil && plan.Event.CorrelationKey == nil {
		a.WorkID = target
	}
	accepted, added, err = c.SubmitAction(ctx, a)
	if err != nil {
		return accepted, false, "", err
	}
	message = strings.ToValidUTF8(plan.Message, "")
	if len(message) > 500 {
		message = strings.ToValidUTF8(message[:500], "")
	}
	return accepted, added, message, nil
}

// refuseInput refuses what an action doesn't take, whichever surface made
// the call. It keeps a secret's value out of an action's Input, and so out
// of the provider and its Event: an action that asks for a secret takes only
// the name it was stored under. And it refuses an opening message to an
// action that takes none, which its provider would drop unseen. If the
// provider can't say what it offers, the call is refused rather than risk
// passing a value on.
func refuseInput(ctx context.Context, p extension.ActionProvider, call extension.ActionCall) error {
	offered, err := p.Actions(ctx, call.Target)
	if err != nil {
		return err
	}
	opens := false
	for _, a := range offered {
		if a.ID == call.Action && a.Opening != "" && a.Secret == "" {
			opens = true
		}
		if a.ID == call.Action && a.Secret != "" && call.Input != a.Secret {
			return &extension.OperationError{Code: "secret_in_input", Message: "this action asks for a secret: store the value in the daemon's secret store and invoke the action with the secret's name"}
		}
	}
	if call.Opening != "" && !opens {
		return &extension.OperationError{Code: "opening_not_taken", Message: "this action takes no opening message"}
	}
	return nil
}

// PriorAction is the Event an earlier invocation of provider's action under
// key accepted into scope, if there was one. One taken on other Work than
// work ("" for the scope itself) is ErrConflict.
func (c *Control) PriorAction(ctx context.Context, scope, work domain.ID, provider, action, key string) (old domain.AcceptedEvent, ok bool, err error) {
	delivery := provider + "/" + action + "/" + key
	if provider == "" || action == "" || !validDelivery(key) || !validDelivery(delivery) {
		return old, false, nil
	}
	err = c.transact(ctx, func(tx storage.Tx) error {
		var e error
		old, ok, e = deliveryDuplicate(tx, domain.Event{Source: extension.ActionSource, DeliveryID: delivery})
		if e != nil || !ok {
			return e
		}
		if s, er := scopeForEvent(tx, old); er != nil || s != scope {
			old, ok = domain.AcceptedEvent{}, false
			return storage.ErrConflict
		}
		if e = sameActionTarget(tx, old, work); e != nil {
			old, ok = domain.AcceptedEvent{}, false
		}
		return e
	})
	return old, ok, err
}
